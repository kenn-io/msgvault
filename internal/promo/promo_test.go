package promo

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// isolate hides the host's opt-out, CI marker and installed applications. It
// returns the user config directory.
func isolate(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	for _, name := range []string{"HOME", "XDG_CONFIG_HOME", "AppData"} {
		t.Setenv(name, home)
	}
	t.Setenv("CI", "")
	t.Setenv(OptOutEnv, "")
	dir, err := os.UserConfigDir()
	require.NoError(t, err)
	return dir
}

func TestClaimSucceedsOncePerDataDir(t *testing.T) {
	isolate(t)
	dir := t.TempDir()
	assert.True(t, Claim(dir, false))
	assert.False(t, Claim(dir, false))
}

func TestClaimFailsWhenFlagCannotBeWritten(t *testing.T) {
	isolate(t)
	assert.False(t, Claim(filepath.Join(t.TempDir(), "missing"), false))
}

func TestClaimSkipsWhenKennAppIsInstalled(t *testing.T) {
	profile := filepath.Join(isolate(t), "Kenn")
	require.NoError(t, os.MkdirAll(profile, 0o700))
	dir := t.TempDir()
	assert.False(t, Claim(dir, false))
	require.NoError(t, os.Remove(profile))
	assert.True(t, Claim(dir, false), "the skipped notice stays unseen")
}

func TestShow(t *testing.T) {
	line := Text + " " + URL + "\n"
	for _, tc := range []struct {
		name                 string
		ci, optOut           string
		disabled             bool
		stdoutTTY, stderrTTY bool
		want                 string
	}{
		{name: "interactive", stdoutTTY: true, stderrTTY: true, want: line},
		{name: "stdout redirected", stderrTTY: true},
		{name: "stderr redirected", stdoutTTY: true},
		{name: "CI", ci: "true", stdoutTTY: true, stderrTTY: true},
		{name: "opted out by variable", optOut: "1", stdoutTTY: true, stderrTTY: true},
		{name: "opted out by config", disabled: true, stdoutTTY: true, stderrTTY: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolate(t)
			t.Setenv("CI", tc.ci)
			t.Setenv(OptOutEnv, tc.optOut)
			dir := t.TempDir()
			var stdout, stderr bytes.Buffer
			isTerminal := func(w io.Writer) bool {
				if w == &stdout {
					return tc.stdoutTTY
				}
				return tc.stderrTTY
			}
			show(dir, tc.disabled, &stdout, &stderr, isTerminal)
			assert.Equal(t, tc.want, stderr.String())
			assert.Empty(t, stdout.String())

			stderr.Reset()
			show(dir, tc.disabled, &stdout, &stderr, isTerminal)
			assert.Empty(t, stderr.String(), "second start")
			t.Setenv(OptOutEnv, "")
			assert.Equal(t, tc.want == "", Claim(dir, false), "a skipped notice stays unseen")
		})
	}
}

func TestShowSkipsNonTerminalWriters(t *testing.T) {
	isolate(t)
	dir := t.TempDir()
	// A redirected stream is still a file, so only a real one tests the check.
	path := filepath.Join(t.TempDir(), "output")
	output, err := os.Create(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = output.Close() })
	Show(dir, false, output, output)
	written, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Empty(t, written)
	assert.True(t, Claim(dir, false))
}
