// Package sqliteutil provides the SQLite driver variant shared by msgvault's
// production store and tests that exercise SQLite query behavior. Builds
// without CGO include no SQLite driver; Available reports which one this is.
package sqliteutil

import (
	"sync/atomic"
	"testing"
)

const (
	driverName             = "msgvault_sqlite3"
	importDriverName       = "msgvault_sqlite3_import"
	FoldFunction           = "msgvault_fold"
	UnicodeLowerFunction   = "msgvault_unicode_lower"
	FTSSegmentFunction     = "msgvault_fts_segment"
	FTSHasUnspacedFunction = "msgvault_fts_has_unspaced"
)

var skipDiskSync atomic.Bool

// SkipDiskSyncForTests makes every later connection of msgvault's drivers stop
// waiting for the disk, whatever its data source name asks for. A TestMain calls
// it when its tests run product code that opens throwaway databases, and must
// also point the home directory at a temporary one. A system crash can corrupt
// a database written this way, so it panics outside a test binary.
func SkipDiskSyncForTests() {
	if !testing.Testing() {
		panic("sqliteutil: SkipDiskSyncForTests called outside a test binary")
	}
	skipDiskSync.Store(true)
}
