//go:build cgo

package duckdbutil

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"

	"github.com/duckdb/duckdb-go/v2"
	"go.kenn.io/msgvault/internal/textutil"

	// Exit with a message instead of crashing on CPUs DuckDB cannot run on.
	_ "go.kenn.io/msgvault/internal/cpucheck"
)

// Available reports whether this build includes the DuckDB driver.
const Available = true

// IsOutOfMemory reports a DuckDB memory or temporary-storage exhaustion error.
func IsOutOfMemory(err error) bool {
	resourceErr, ok := errors.AsType[*duckdb.Error](err)
	return ok && resourceErr.Type == duckdb.ErrorTypeOutOfMemory
}

// MapEntries returns the keys and values of a scanned MAP. ok is false for a
// value of another type.
func MapEntries(value any) (keys, values []any, ok bool) {
	entries, ok := value.(duckdb.OrderedMap)
	return entries.Keys(), entries.Values(), ok
}

var statementKinds = map[duckdb.StmtType]StatementKind{
	duckdb.STATEMENT_TYPE_SELECT:  StatementSelect,
	duckdb.STATEMENT_TYPE_EXPLAIN: StatementExplain,
	duckdb.STATEMENT_TYPE_MULTI:   StatementPivot,
}

// ClassifyStatement returns the kind of the one statement in query, as DuckDB
// parses it, without running it.
func ClassifyStatement(conn *sql.Conn, query string) (StatementKind, error) {
	kind := StatementOther
	err := conn.Raw(func(driverConn any) error {
		duckConn, ok := driverConn.(*duckdb.Conn)
		if !ok {
			return fmt.Errorf("classify statement: unexpected connection type %T", driverConn)
		}
		// Prepare, unlike PrepareContext, refuses text with several statements
		// instead of running all but the last.
		prepared, err := duckConn.Prepare(query)
		if err != nil {
			if _, ok := errors.AsType[*duckdb.Error](err); ok {
				return fmt.Errorf("prepare statement: %w", err)
			}
			return errors.Join(ErrNotSingleStatement, err)
		}
		defer func() { _ = prepared.Close() }()
		stmt, ok := prepared.(*duckdb.Stmt)
		if !ok {
			return fmt.Errorf("classify statement: unexpected statement type %T", prepared)
		}
		native, err := stmt.StatementType()
		if err != nil {
			return fmt.Errorf("classify statement: %w", err)
		}
		kind = statementKinds[native] // StatementOther when not listed
		return nil
	})
	return kind, err
}

type duckAccentFold struct{ varchar duckdb.TypeInfo }

func (f duckAccentFold) Config() duckdb.ScalarFuncConfig {
	return duckdb.ScalarFuncConfig{InputTypeInfos: []duckdb.TypeInfo{f.varchar}, ResultTypeInfo: f.varchar}
}

func (duckAccentFold) Executor() duckdb.ScalarFuncExecutor {
	return duckdb.ScalarFuncExecutor{RowExecutor: func(values []driver.Value) (any, error) {
		value, ok := values[0].(string)
		if !ok {
			return nil, fmt.Errorf("msgvault_fold: expected string, got %T", values[0])
		}
		return textutil.FoldAccents(value), nil
	}}
}

// RegisterFold installs the same Latin accent folding used by SQLite.
func RegisterFold(ctx context.Context, db *sql.DB) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	varchar, err := duckdb.NewTypeInfo(duckdb.TYPE_VARCHAR)
	if err != nil {
		return fmt.Errorf("create VARCHAR type for msgvault_fold: %w", err)
	}
	if err := duckdb.RegisterScalarUDF(conn, "msgvault_fold", duckAccentFold{varchar}); err != nil {
		return fmt.Errorf("register msgvault_fold: %w", err)
	}
	return nil
}

// DecimalText returns the exact plain-number text of a DECIMAL value scanned
// from DuckDB. It reports false for any other value.
func DecimalText(value any) (string, bool) {
	decimal, ok := value.(duckdb.Decimal)
	if !ok {
		return "", false
	}
	return decimal.String(), true
}
