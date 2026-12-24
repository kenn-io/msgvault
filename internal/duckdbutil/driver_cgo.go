//go:build cgo

package duckdbutil

import (
	"database/sql"
	"errors"
	"fmt"

	"github.com/duckdb/duckdb-go/v2"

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
