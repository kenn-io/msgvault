package cmd

import (
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/deletion"
)

func TestDeduplicateDeletionsProbeWriteFailure(t *testing.T) {
	const childDir = "MSGVAULT_TEST_DELETIONS_PROBE_DIR"
	if dir := os.Getenv(childDir); dir != "" {
		signal.Ignore(syscall.SIGXFSZ)
		require.NoError(t, syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: 0, Max: 0}))
		err := checkDeletionsDir(dir)
		require.ErrorIs(t, err, syscall.EFBIG)
		assert.ErrorContains(t, err, dir)
		return
	}
	dir := filepath.Join(t.TempDir(), "deletions")
	mgr, err := deletion.NewManager(dir)
	require.NoError(t, err)
	executable, err := os.Executable()
	require.NoError(t, err)
	child := exec.CommandContext(t.Context(), executable, "-test.run=^TestDeduplicateDeletionsProbeWriteFailure$")
	child.Env = append(os.Environ(), childDir+"="+dir)
	output, err := child.CombinedOutput()
	require.NoError(t, err, "%s", output)
	entries, err := os.ReadDir(mgr.PendingDir())
	require.NoError(t, err)
	assert.Empty(t, entries)
}
