//go:build !windows

package cmd

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDaemonCLIImportCancelBeforeChildReadsRequest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "importer")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\nprintf 'ready\\n'\nIFS= read -r request || exit 1\nexit 130\n"), 0o700))
	previous := daemonCLIExecutableResolver
	daemonCLIExecutableResolver = func() (string, error) { return path, nil }
	t.Cleanup(func() { daemonCLIExecutableResolver = previous })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var events []string
	err := runDaemonCLISubprocessStreamWithEnv(ctx, []string{"import-mbox"}, nil, "", func(stream, data string) error {
		events = append(events, stream+"="+data)
		if stream == "stdout" && strings.Contains(data, "ready") {
			cancel()
		}
		return nil
	})
	require.EqualError(t, err, cliSubprocessExitSentinel)
	require.Contains(t, events, "outcome=interrupted")
}

func TestDaemonCLIImportCancelAllowsCheckpoint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "importer")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\nprintf 'ready\\n'\nIFS= read -r request || exit 1\nprintf 'checkpoint saved\\n'\nexit 130\n"), 0o700))
	previous := daemonCLIExecutableResolver
	daemonCLIExecutableResolver = func() (string, error) { return path, nil }
	t.Cleanup(func() { daemonCLIExecutableResolver = previous })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var output strings.Builder
	var outcomes []string
	err := runDaemonCLISubprocessStreamWithEnv(ctx, []string{"import-mbox"}, nil, "", func(stream, data string) error {
		if stream == "stdout" {
			output.WriteString(data)
			if strings.Contains(output.String(), "ready") {
				cancel()
			}
		}
		if stream == "outcome" {
			outcomes = append(outcomes, data)
		}
		return nil
	})
	require.EqualError(t, err, cliSubprocessExitSentinel)
	require.Contains(t, output.String(), "checkpoint saved")
	require.Contains(t, outcomes, "interrupted")
}

func TestDaemonCLIImportCancelKeepsFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "importer")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\nprintf 'ready\\n'\nIFS= read -r request || exit 1\nprintf 'disk full\\n' >&2\nexit 3\n"), 0o700))
	previous := daemonCLIExecutableResolver
	daemonCLIExecutableResolver = func() (string, error) { return path, nil }
	t.Cleanup(func() { daemonCLIExecutableResolver = previous })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var diagnostics strings.Builder
	var outcomes []string
	err := runDaemonCLISubprocessStreamWithEnv(ctx, []string{"import-mbox"}, nil, "", func(stream, data string) error {
		if stream == "stdout" && strings.Contains(data, "ready") {
			cancel()
		}
		if stream == "stderr" {
			diagnostics.WriteString(data)
		}
		if stream == "outcome" {
			outcomes = append(outcomes, data)
		}
		return nil
	})
	require.EqualError(t, err, cliSubprocessExitSentinel)
	require.Contains(t, diagnostics.String(), "disk full")
	require.NotContains(t, outcomes, "interrupted")
}
