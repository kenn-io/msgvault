package cmd

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestDaemonInvocationDoesNotReadProcessStderr(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	adapter := &storeAPIAdapter{config: testConfigValue(), logger: logger}
	ctx := t.Context()
	var workers sync.WaitGroup
	workers.Go(func() {
		for range 100 {
			loggerFromContext(adapter.invocationContext(ctx)).Info("daemon work")
		}
	})
	// Output capture replaces the process stream while daemon work continues
	// with its own logger, as it does after an account-merge request returns.
	for range 10 {
		finish := captureStderr(t)
		assert.Empty(t, finish())
	}
	workers.Wait()
	assert.Equal(t, 100, strings.Count(logs.String(), "daemon work"))
}

func TestDaemonInvocationWithoutLoggerDiscardsLogs(t *testing.T) {
	adapter := &storeAPIAdapter{config: testConfigValue()}
	ctx := adapter.invocationContext(t.Context())
	assert.NotNil(t, invocationFromContext(ctx).logger)
	assert.False(t, loggerFromContext(ctx).Enabled(ctx, slog.LevelError))
}
