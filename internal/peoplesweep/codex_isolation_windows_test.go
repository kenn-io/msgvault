//go:build windows

package peoplesweep

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCodexWindowsSnapshotPreservesExecutableSuffix(t *testing.T) {
	must := require.New(t)
	executable, _ := buildCodexIsolationExecutableFixture(t, codexIsolationExecutableFixture{
		version: codexIsolationFixtureVersion,
	})
	verified, _, err := snapshotCodexExecutable(executable)
	must.NoError(err)
	t.Cleanup(func() { must.NoError(verified.Close()) })
	assert.Equal(t, ".exe", filepath.Ext(verified.path))
}

func TestCodexWindowsVersionTimeoutTerminatesDescendantJob(t *testing.T) {
	must := require.New(t)
	lifeline := newCodexFixtureLifeline(t)
	executable, contents := buildCodexIsolationExecutableFixture(t, codexIsolationExecutableFixture{
		version: codexIsolationFixtureVersion, mode: "descendant", address: lifeline.address,
	})
	attestation, err := prepareReleasedCodexIsolation(
		executable, CodexExecutionBoundaryV1, codexIsolationFixtureRegistry(contents),
	)
	must.NoError(err)
	t.Cleanup(func() { must.NoError(attestation.Close()) })

	_, err = codexExecutableVersion(t.Context(), attestation.VerifiedExecutable(), codexFixtureDeadline)
	must.Error(err)
	assertCodexFixtureKilled(t, lifeline.connected(t), "the Job Object must terminate the stdout-holding descendant")
}
