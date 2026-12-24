package mcptest

import (
	"bytes"
	"log/slog"
	"testing"
)

func CaptureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	previousLogger := slog.Default()
	logs := &bytes.Buffer{}
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })
	return logs
}
