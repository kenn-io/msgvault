//go:build fts5 && sqlite_vec

package cmd

import (
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/evalcmd/evaltest"
)

// TestRunEval_StopsOnCrossSourceIDCollisions drives the whole command, so the
// guard is pinned at the call site and not just in its own helper. Without it
// the run completes and reports a perfect MRR for q1: the whatsapp message
// carries the gmail message's id, so its hit is scored against the gmail
// message's judgment.
func TestRunEval_StopsOnCrossSourceIDCollisions(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	dir := t.TempDir()
	evaltest.TwoSourceArchive(t, dir, true)
	testCtx := configureEvalRun(t, dir,
		"q1 0 <shared@example.com> 1\n",
		"q1\trenewal\n")

	cmd := &cobra.Command{}
	cmd.SetContext(testCtx)

	err := runEval(cmd, nil)
	require.Error(err, "the run must stop rather than print a number it cannot justify")
	assert.Contains(err.Error(), "more than one connected source")
	assert.Contains(err.Error(), "--doc-key=message")
}
