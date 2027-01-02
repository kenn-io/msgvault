package sqliteutil

import (
	"encoding/binary"
	"errors"
	"fmt"
	"time"
)

const TimestampKeyFunction = "msgvault_timestamp_key"

// ZeroTimeJulianDay is the SQLite SQL literal for Go's zero timestamp.
const ZeroTimeJulianDay = "1721425.5"

// TimestampKey encodes a typed query instant, including the zero-time bound.
// Stored timestamp parsing separately treats zero as unavailable.
func TimestampKey(instant time.Time) []byte {
	key := make([]byte, 12)
	// Flipping the sign bit makes unsigned byte order match signed seconds.
	binary.BigEndian.PutUint64(key, uint64(instant.Unix())^(uint64(1)<<63)) // #nosec G115 -- intentional two's-complement conversion for signed ordering.
	binary.BigEndian.PutUint32(key[8:], uint32(instant.Nanosecond()))       // #nosec G115 -- time.Time.Nanosecond is in [0, 999999999].
	return key
}

// ParseTime parses a datetime string from SQLite into time.Time.
// Uses the same comprehensive format list as dbTimeLayouts in sync.go.
func ParseTime(s string) time.Time {
	// Same formats as dbTimeLayouts - order matters: more specific first
	layouts := []string{
		"2006-01-02 15:04:05.999999999-07:00", // space-separated with fractional seconds and TZ
		"2006-01-02T15:04:05.999999999-07:00", // T-separated with fractional seconds and TZ
		"2006-01-02 15:04:05.999999999",       // space-separated with fractional seconds
		"2006-01-02T15:04:05.999999999",       // T-separated with fractional seconds
		"2006-01-02 15:04:05",                 // SQLite datetime('now') format
		"2006-01-02T15:04:05",                 // T-separated basic
		"2006-01-02 15:04",                    // space-separated without seconds
		"2006-01-02T15:04",                    // T-separated without seconds
		"2006-01-02",                          // date only
		time.RFC3339,                          // e.g., "2006-01-02T15:04:05Z"
		time.RFC3339Nano,                      // e.g., "2006-01-02T15:04:05.999999999Z07:00"
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

// NullableTimestamp is a sql.Scanner that accepts time.Time (pgx/v5
// stdlib for TIMESTAMP/TIMESTAMPTZ), string, []byte (SQLite for
// computed COALESCE expressions whose declared datetime affinity is
// lost), and nil. The sql.NullTime path that previously covered both
// drivers is not sufficient for SQLite: when SELECT COALESCE(...) is
// used over datetime columns, go-sqlite3 may surface the value as
// TEXT because the COALESCE result has no column type info, and
// NullTime's Scan rejects strings.
type NullableTimestamp struct {
	Time  time.Time
	Valid bool
}

// Scan implements sql.Scanner. Strings and []byte are parsed via
// ParseTime which already enumerates every layout SQLite emits;
// unparseable values are treated as "not valid" rather than a hard
// error so a single malformed row does not abort an entire listing.
func (n *NullableTimestamp) Scan(src any) error {
	if src == nil {
		n.Time, n.Valid = time.Time{}, false
		return nil
	}
	switch v := src.(type) {
	case time.Time:
		n.Time, n.Valid = v.UTC(), !v.IsZero()
		return nil
	case string:
		t := ParseTime(v)
		n.Time, n.Valid = t, !t.IsZero()
		return nil
	case []byte:
		t := ParseTime(string(v))
		n.Time, n.Valid = t, !t.IsZero()
		return nil
	default:
		return fmt.Errorf("nullableTimestamp: unsupported scan type %T", src)
	}
}

// RequiredTimestamp rejects missing or malformed values. Feed watermarks are
// cursor state, so silently treating corruption as a zero timestamp would make
// consumers replay or skip data.
type RequiredTimestamp struct {
	Time time.Time
}

func (r *RequiredTimestamp) Scan(src any) error {
	var timestamp NullableTimestamp
	if err := timestamp.Scan(src); err != nil {
		return fmt.Errorf("content_changed_at: %w", err)
	}
	if !timestamp.Valid {
		return errors.New("content_changed_at is NULL or is not a valid timestamp")
	}
	r.Time = timestamp.Time
	return nil
}

// Ptr returns a copy of the scanned value, or nil for a missing timestamp.
func (n *NullableTimestamp) Ptr() *time.Time {
	if !n.Valid {
		return nil
	}
	t := n.Time
	return &t
}
