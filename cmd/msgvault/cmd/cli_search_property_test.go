//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package cmd

import (
	"bytes"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"
)

type cliSearchFailWriter struct {
	remaining int
}

func (w *cliSearchFailWriter) Write(p []byte) (int, error) {
	n := min(w.remaining, len(p))
	w.remaining -= n
	if n < len(p) {
		return n, io.ErrClosedPipe
	}
	return n, nil
}

func TestCLISearchOutputErrors(t *testing.T) {
	if helpTestSubprocess(t) {
		return
	}
	ensureHelpLayout(rootCmd)
	hegel.Test(t, func(ht *hegel.T) {
		asJSON := hegel.Draw(ht, hegel.Booleans())
		query := "zzzxqvzzzxqv " + hegel.Draw(ht, hegel.Text())
		if hegel.Draw(ht, hegel.Booleans()) {
			query += " message"
		}
		args := []string{"cli", "search"}
		if asJSON {
			args = append(args, "--json")
		}
		args = append(args, "--", query)
		complete, diagnostic, err := executeCLIDiscovery(ht, args...)
		require.NoError(ht, err, "%s", diagnostic)
		require.NotEmpty(ht, complete)
		cutoff := hegel.Draw(ht, hegel.Integers(0, len(complete)-1))
		rootCmd.SetOut(&cliSearchFailWriter{remaining: cutoff})
		var stderr bytes.Buffer
		rootCmd.SetErr(&stderr)
		rootCmd.SetArgs(args)
		require.ErrorIs(ht, executeRootContext(t.Context(), rootCmd), io.ErrClosedPipe)
		assert.NotContains(ht, stderr.String(), "Usage:")
		// Each case indexes the whole command tree twice.
	}, hegel.WithTestCases(10))
}
