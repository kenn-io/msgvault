// Package sqliteutil provides the SQLite driver variant shared by msgvault's
// production store and tests that exercise SQLite query behavior. Builds
// without CGO include no SQLite driver; Available reports which one this is.
package sqliteutil

import "sync/atomic"

const (
	driverName           = "msgvault_sqlite3"
	importDriverName     = "msgvault_sqlite3_import"
	FoldFunction         = "msgvault_fold"
	UnicodeLowerFunction = "msgvault_unicode_lower"
)

var skipDiskSync atomic.Bool

// SkipDiskSyncForTests makes every later connection of msgvault's drivers stop
// waiting for the disk, whatever its data source name asks for. A TestMain calls
// it when its tests run product code that opens throwaway databases. It is not
// for production use: a system crash can then corrupt a database.
func SkipDiskSyncForTests() { skipDiskSync.Store(true) }
