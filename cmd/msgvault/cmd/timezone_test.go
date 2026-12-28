package cmd

import (
	"flag"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const localTimezoneTestEnv = "MSGVAULT_TEST_LOCAL_TIMEZONE"

// runInTimezoneProcess reruns only this test with its timezone set in TestMain.
// It returns true in the parent after the child has finished all assertions.
func runInTimezoneProcess(t *testing.T, zone string) bool {
	t.Helper()
	if os.Getenv(localTimezoneTestEnv) == zone {
		return false
	}
	executable, err := os.Executable()
	require.NoError(t, err)
	parts := strings.Split(t.Name(), "/")
	for i, part := range parts {
		parts[i] = "^" + regexp.QuoteMeta(part) + "$"
	}
	args := []string{"-test.run=" + strings.Join(parts, "/"), "-test.count=1", "-test.v"}
	if deadline, ok := t.Deadline(); ok {
		args = append(args, "-test.timeout="+time.Until(deadline).String())
	}
	if coverDir := flag.Lookup("test.gocoverdir"); coverDir != nil && coverDir.Value.String() != "" {
		// Go merges the child's counters into the parent's final coverage report.
		args = append(args, "-test.gocoverdir="+coverDir.Value.String())
	}
	child := exec.CommandContext(t.Context(), executable, args...)
	child.Env = append(os.Environ(), "TZ="+zone, localTimezoneTestEnv+"="+zone)
	output, err := child.CombinedOutput()
	require.NoError(t, err, "%s", output)
	t.Logf("%s", output)
	return true
}
