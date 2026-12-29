// Package logtest captures structured log records for tests.
package logtest

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"log/slog"
	"testing"
)

// Capture installs a JSON handler over buf as the default slog logger at
// debug level for the duration of a test. Cleanup restores the previous default.
func Capture(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(
		&buf, &slog.HandlerOptions{Level: slog.LevelDebug},
	)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// Decode returns the JSON records in the captured output.
func Decode(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	dec := jsontext.NewDecoder(bytes.NewReader(buf.Bytes()), jsontext.AllowDuplicateNames(true))
	for {
		var rec map[string]any
		if err := json.UnmarshalDecode(dec, &rec); err != nil {
			break
		}
		out = append(out, rec)
	}
	return out
}
