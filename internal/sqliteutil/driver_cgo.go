//go:build cgo

package sqliteutil

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/mattn/go-sqlite3"
	"go.kenn.io/kit/search/textmatch"
	"go.kenn.io/msgvault/internal/sqldialect"
)

// Available reports whether this build includes the SQLite driver.
const Available = true

// IsSQLitePermissionError checks the system errno that go-sqlite3 stores
// on its errors without exposing it through Unwrap.
func IsSQLitePermissionError(err error) bool {
	sqliteErr, ok := errors.AsType[sqlite3.Error](err)
	return ok && (sqliteErr.Code == sqlite3.ErrPerm || errors.Is(sqliteErr.SystemErrno, os.ErrPermission))
}

// DefaultJournalSizeLimit bounds how large SQLite keeps a reset WAL file on
// disk after a checkpoint returns to frame 0. 64 MiB leaves headroom for
// ordinary sync writes while reclaiming multi-GB WAL spikes automatically.
const DefaultJournalSizeLimit int64 = 64 << 20

var registerDriverOnce sync.Once

// ApplyTestDiskSync turns off disk syncs on conn after SkipDiskSyncForTests.
// Otherwise it does nothing.
func ApplyTestDiskSync(conn *sqlite3.SQLiteConn) error {
	if !skipDiskSync.Load() {
		return nil
	}
	if _, err := conn.Exec("PRAGMA synchronous = OFF", nil); err != nil {
		return fmt.Errorf("turn off disk syncs for tests: %w", err)
	}
	return nil
}

// RegisterUnicodeLower installs both deterministic text functions used by metadata search.
func RegisterUnicodeLower(conn *sqlite3.SQLiteConn) error {
	if err := conn.RegisterFunc(FoldFunction, textmatch.Fold, true); err != nil {
		return fmt.Errorf("register %s: %w", FoldFunction, err)
	}
	if err := conn.RegisterFunc(UnicodeLowerFunction, strings.ToLower, true); err != nil {
		return fmt.Errorf("register %s: %w", UnicodeLowerFunction, err)
	}
	return nil
}

// RegisterFunctions installs the deterministic functions used by Store queries.
// Custom connections used with Store must install the same function set.
func RegisterFunctions(conn *sqlite3.SQLiteConn) error {
	if err := RegisterUnicodeLower(conn); err != nil {
		return err
	}
	if err := conn.RegisterFunc(TimestampKeyFunction, timestampKey, true); err != nil {
		return fmt.Errorf("register %s: %w", TimestampKeyFunction, err)
	}
	if err := conn.RegisterFunc(FTSSegmentFunction, ftsSegment, true); err != nil {
		return fmt.Errorf("register %s: %w", FTSSegmentFunction, err)
	}
	if err := conn.RegisterFunc(FTSHasUnspacedFunction, ftsHasUnspaced, true); err != nil {
		return fmt.Errorf("register %s: %w", FTSHasUnspacedFunction, err)
	}
	return nil
}

func ftsSegment(value any) any {
	switch v := value.(type) {
	case string:
		return sqldialect.SegmentSQLiteFTSText(v)
	case []byte:
		return sqldialect.SegmentSQLiteFTSText(string(v))
	default:
		return value
	}
}

func ftsHasUnspaced(value any) bool {
	switch v := value.(type) {
	case string:
		return sqldialect.HasUnspacedText(v)
	case []byte:
		return sqldialect.HasUnspacedText(string(v))
	default:
		return false
	}
}

// DriverName returns a go-sqlite3 driver whose every connection configures
// journal_size_limit and exposes the deterministic functions used by Store
// queries.
func DriverName() string {
	registerDriverOnce.Do(func() {
		sql.Register(driverName, &writeCacheDriver{base: &sqlite3.SQLiteDriver{
			ConnectHook: func(conn *sqlite3.SQLiteConn) error {
				if err := ApplyTestDiskSync(conn); err != nil {
					return err
				}
				if err := setJournalSizeLimit(conn, DefaultJournalSizeLimit); err != nil {
					return err
				}
				if err := RegisterFunctions(conn); err != nil {
					return err
				}
				return preloadMetadataFTS(conn)
			},
		}})
	})
	return driverName
}

var registerImportDriverOnce sync.Once

// ImportDriverName returns a go-sqlite3 driver for files that another program
// wrote. The views of such a file cannot use the functions and virtual tables
// that msgvault adds to every connection in the process, such as vector search.
func ImportDriverName() string {
	registerImportDriverOnce.Do(func() {
		sql.Register(importDriverName, &sqlite3.SQLiteDriver{
			ConnectHook: func(conn *sqlite3.SQLiteConn) error {
				if _, err := conn.Exec("PRAGMA trusted_schema = OFF", nil); err != nil {
					return fmt.Errorf("set trusted_schema: %w", err)
				}
				return nil
			},
		})
	})
	return importDriverName
}

func setJournalSizeLimit(conn *sqlite3.SQLiteConn, limitBytes int64) error {
	rows, err := conn.Query(fmt.Sprintf("PRAGMA journal_size_limit = %d", limitBytes), nil)
	if err != nil {
		return fmt.Errorf("set journal_size_limit: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close journal_size_limit result: %w", err)
	}
	return nil
}

// timestampKey returns an exact sortable instant, or SQL NULL for absent,
// invalid and zero timestamps, matching the Store's nullable timestamp reader.
// Separate seconds and nanoseconds retain dates outside UnixNano's range.
func timestampKey(value any) []byte {
	var text string
	switch value := value.(type) {
	case string:
		text = value
	case []byte:
		text = string(value)
	default:
		return nil
	}
	parsed := ParseTime(text)
	if parsed.IsZero() {
		return nil
	}
	return TimestampKey(parsed)
}
