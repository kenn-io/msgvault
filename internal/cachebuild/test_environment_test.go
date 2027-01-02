package cachebuild

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	_ "time/tzdata"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/clirun"
	"go.kenn.io/msgvault/internal/duckdbutil"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestMain(m *testing.M) {
	duckdbutil.SkipExtensionSignaturesForTest()
	os.Exit(testutil.RunWithTempHome(m, func(root, home string) error {
		publishedCaches.root = filepath.Join(root, "published")
		return errors.Join(os.Setenv("MSGVAULT_HOME", home), os.Unsetenv(clirun.EnvBeeperToken))
	}))
}

func captureStdout(t *testing.T) func() string {
	t.Helper()
	origStdout := os.Stdout
	r, w, err := os.Pipe()
	require.NoError(t, err, "create pipe")
	os.Stdout = w

	// Drain the read side concurrently so writers never block.
	type result struct {
		data []byte
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		data, readErr := io.ReadAll(r)
		ch <- result{data, readErr}
	}()

	return func() string {
		_ = w.Close()
		os.Stdout = origStdout
		res := <-ch
		_ = r.Close()
		require.NoError(t, res.err, "read captured stdout")
		return string(res.data)
	}
}

func captureStderrDuring(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stderr
	r, w, err := os.Pipe()
	require.NoError(t, err, "create stderr pipe")
	os.Stderr = w
	t.Cleanup(func() { os.Stderr = old })

	fn()

	require.NoError(t, w.Close(), "close stderr writer")
	os.Stderr = old
	var buf bytes.Buffer
	_, err = io.Copy(&buf, r)
	require.NoError(t, err, "read stderr")
	require.NoError(t, r.Close(), "close stderr reader")
	return buf.String()
}
