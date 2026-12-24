package duckdbutil

import "errors"

// StatementKind is how DuckDB classifies a statement.
type StatementKind int

const (
	// StatementOther is any statement that is not listed here.
	StatementOther StatementKind = iota
	// StatementSelect also covers DESCRIBE, SHOW, SUMMARIZE, and VALUES.
	StatementSelect
	StatementExplain
	// StatementPivot is a statement that contains a PIVOT whose columns DuckDB
	// must look up first. The rest of the statement can still write.
	StatementPivot
)

// ErrNotSingleStatement reports text that DuckDB does not read as one statement.
var ErrNotSingleStatement = errors.New("not a single SQL statement")
