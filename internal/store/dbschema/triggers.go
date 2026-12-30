package dbschema

import "database/sql"

// TriggerDB runs trigger DDL and reads the table metadata it depends on.
// The caller supplies the schema migration's context-bound transaction.
type TriggerDB interface {
	Exec(query string, args ...any) (sql.Result, error)
	QueryRow(query string, args ...any) *sql.Row
}
