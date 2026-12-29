//go:build !cgo

package store

// No SQLite driver errors can occur in a PostgreSQL-only build.
func isSQLiteError(error, string) bool          { return false }
func (d *SQLiteDialect) IsBusyError(error) bool { return false }
