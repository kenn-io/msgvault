//go:build !cgo

package sqliteutil

// Available reports whether this build includes the SQLite driver.
const Available = false

// IsSQLitePermissionError always returns false without the SQLite driver.
func IsSQLitePermissionError(error) bool { return false }

// DriverName returns the unregistered name; database/sql rejects SQLite opens.
func DriverName() string { return driverName }

// ImportDriverName returns the unregistered name; database/sql rejects SQLite opens.
func ImportDriverName() string { return importDriverName }
