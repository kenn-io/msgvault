// Package tuitest provides shared Bubble Tea command and action fixtures.
package tuitest

import (
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"
)

func CommandMessage[T any](t *testing.T, cmd tea.Cmd) T {
	t.Helper()
	for _, msg := range RunBatch(t, cmd) {
		if typed, ok := msg.(T); ok {
			return typed
		}
	}
	require.FailNow(t, "command did not return expected People message")
	var zero T
	return zero
}
