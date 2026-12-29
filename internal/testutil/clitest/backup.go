package clitest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/cachebuild"
)

// BuilderLockFree reports whether the builder lock is free by taking and
// dropping it.
func BuilderLockFree(t *testing.T, analyticsDir string) bool {
	t.Helper()
	probe, err := cachebuild.CacheBuilderFileLock(analyticsDir)
	require.NoError(t, err)
	got, err := probe.TryLock()
	require.NoError(t, err)
	if got {
		require.NoError(t, probe.Unlock())
	}
	return got
}
